// Package operatoraccess describes every protected API operation and authorization class for tests.
package operatoraccess

// Class is the authorization class of a protected operation. Consumers derive
// the required OpenAPI response statuses from the class.
type Class string

const (
	// AuthenticatedRead: anonymous 401; any authenticated role 2xx. No 403.
	AuthenticatedRead Class = "authenticated-read"
	// RouterAdmin: anonymous 401; editor 403; admin 2xx (router-level gate).
	RouterAdmin Class = "router-admin"
	// HandlerAdmin: anonymous 401; editor 403; admin 2xx (handler-level gate).
	HandlerAdmin Class = "handler-admin"
	// FreshAnyRole: anonymous 401; any authenticated role with a fresh token 2xx.
	// No role-only 403 (policy 403s like guard/disclosure blocks are not role 403s).
	FreshAnyRole Class = "fresh-any-role"
	// FreshNonViewer: anonymous 401; viewer 403; fresh editor or admin 2xx.
	FreshNonViewer Class = "fresh-non-viewer"
	// FreshTargetApproval: anonymous 401, fresh User without target approval 403.
	// Access control tests use the disabled assembly. The feature's own
	// integration test covers success with a real target approval.
	FreshTargetApproval Class = "fresh-target-approval"
	// ConditionalSavedStatementMutation: anonymous 401; editor 2xx only for own
	// personal statements, 403 for shared templates, 404 for others' personal
	// statements; admin 2xx for shared templates and own personal statements,
	// 404 for others' personal statements. Not a uniform admin-only gate.
	ConditionalSavedStatementMutation Class = "conditional-saved-statement-mutation"
	// ConditionalApprovalDecision: anonymous 401; viewer 403; non-eligible
	// editor (or no matching workflow policy) 403; assigned non-self stage
	// approver editor under an active matching workflow policy 2xx; admin 2xx
	// (fallback or assigned admin stage).
	ConditionalApprovalDecision Class = "conditional-approval-decision"
)

// Operation describes one protected operation.
type Operation struct {
	Class       Class  // authorization class
	Method      string // HTTP method (GET/POST/PUT/PATCH/DELETE)
	Path        string // canonical OpenAPI path, e.g. /resources/{id}
	RequestPath string // concrete request path for boundary tests, e.g. /resources/1
}

// RequiredOpenAPIResponses returns the status codes every consumer must
// document for an operation of the given class: 401 for every protected
// operation, 403 for the admin-gated classes, and 403+404 for the conditional
// saved-statement mutations. The result is a fresh slice.
func (c Class) RequiredOpenAPIResponses() []string {
	switch c {
	case RouterAdmin, HandlerAdmin, FreshNonViewer, FreshTargetApproval, ConditionalApprovalDecision:
		return []string{"401", "403"}
	case ConditionalSavedStatementMutation:
		return []string{"401", "403", "404"}
	default:
		return []string{"401"}
	}
}

// All returns every protected operation. The slice and its elements are fresh;
// callers may not mutate shared state.
func All() []Operation {
	return []Operation{
		// Authenticated inventory reads.
		{AuthenticatedRead, "GET", "/overview/summary", "/overview/summary"},
		{AuthenticatedRead, "GET", "/resources", "/resources"},
		{AuthenticatedRead, "GET", "/resources/{id}", "/resources/1"},
		{AuthenticatedRead, "GET", "/resources/{id}/profile", "/resources/1/profile"},
		{AuthenticatedRead, "GET", "/resource-probe-configs", "/resource-probe-configs"},
		{AuthenticatedRead, "GET", "/resources/{id}/probe-config", "/resources/1/probe-config"},
		{AuthenticatedRead, "GET", "/resources/{id}/relations", "/resources/1/relations"},
		{AuthenticatedRead, "GET", "/resources/{id}/relation-rules", "/resources/1/relation-rules"},
		{AuthenticatedRead, "GET", "/resources/{id}/members", "/resources/1/members"},
		{AuthenticatedRead, "GET", "/resources/{id}/topology", "/resources/1/topology"},
		{AuthenticatedRead, "GET", "/resources/{id}/blast-radius", "/resources/1/blast-radius"},
		{AuthenticatedRead, "GET", "/environments/{id}/topology", "/environments/1/topology"},
		// Dictionary reads.
		{AuthenticatedRead, "GET", "/environments", "/environments"},
		{AuthenticatedRead, "GET", "/owners", "/owners"},
		{AuthenticatedRead, "GET", "/teams", "/teams"},
		{AuthenticatedRead, "GET", "/roles", "/roles"},
		{AuthenticatedRead, "GET", "/resource-types", "/resource-types"},
		{AuthenticatedRead, "GET", "/relation-types", "/relation-types"},
		{AuthenticatedRead, "GET", "/lifecycle-statuses", "/lifecycle-statuses"},
		{AuthenticatedRead, "GET", "/health-statuses", "/health-statuses"},
		{AuthenticatedRead, "GET", "/resource-subtypes", "/resource-subtypes?resourceType=host"},
		// Personal query credentials require a current human session. Issuance
		// additionally requires the construction-time capability.
		{FreshAnyRole, "GET", "/me/ai-query-executions", "/me/ai-query-executions"},
		{AuthenticatedRead, "GET", "/me/machine-principals", "/me/machine-principals"},
		{FreshAnyRole, "POST", "/me/machine-principals", "/me/machine-principals"},
		{FreshAnyRole, "POST", "/me/machine-credentials/{credentialId}/revoke", "/me/machine-credentials/1/revoke"},
		// Self-service account security & profile (fresh operator session only, never machine credentials).
		{FreshAnyRole, "GET", "/me/profile", "/me/profile"},
		{FreshAnyRole, "PATCH", "/me/profile", "/me/profile"},
		{FreshAnyRole, "GET", "/security-policy/me", "/security-policy/me"},
		{FreshAnyRole, "POST", "/me/password", "/me/password"},
		{FreshAnyRole, "POST", "/me/sessions/revoke-all", "/me/sessions/revoke-all"},
		{FreshAnyRole, "GET", "/me/mfa/totp", "/me/mfa/totp"},
		{FreshAnyRole, "POST", "/me/mfa/totp/enroll", "/me/mfa/totp/enroll"},
		{FreshAnyRole, "POST", "/me/mfa/totp/verify", "/me/mfa/totp/verify"},
		{FreshAnyRole, "POST", "/me/mfa/totp/recovery-codes/regenerate", "/me/mfa/totp/recovery-codes/regenerate"},
		{FreshAnyRole, "POST", "/me/mfa/totp/disable", "/me/mfa/totp/disable"},
		// Query-targets list.
		{AuthenticatedRead, "GET", "/query-targets", "/query-targets"},
		// Router-admin inventory mutations.
		{RouterAdmin, "POST", "/admin/ingestions/preview", "/admin/ingestions/preview"},
		{RouterAdmin, "POST", "/admin/ingestions/confirm", "/admin/ingestions/confirm"},
		{RouterAdmin, "POST", "/resources", "/resources"},
		{RouterAdmin, "PATCH", "/resources/{id}", "/resources/1"},
		{RouterAdmin, "POST", "/resources/{id}/health-observations", "/resources/1/health-observations"},
		{RouterAdmin, "POST", "/resources/{id}/archive", "/resources/1/archive"},
		{RouterAdmin, "POST", "/resources/{id}/unarchive", "/resources/1/unarchive"},
		{RouterAdmin, "PUT", "/resources/{id}/profile", "/resources/1/profile"},
		{RouterAdmin, "PATCH", "/resources/{id}/profile", "/resources/1/profile"},
		{RouterAdmin, "DELETE", "/resources/{id}/profile", "/resources/1/profile"},
		{RouterAdmin, "PUT", "/resources/{id}/probe-config", "/resources/1/probe-config"},
		{RouterAdmin, "DELETE", "/resources/{id}/probe-config", "/resources/1/probe-config"},
		{RouterAdmin, "POST", "/resources/{id}/relations", "/resources/1/relations"},
		{RouterAdmin, "DELETE", "/resource-relations/{id}", "/resource-relations/1"},
		// Router-admin audit reads and controlled export.
		{RouterAdmin, "GET", "/audit-events", "/audit-events"},
		{RouterAdmin, "GET", "/audit-events/export", "/audit-events/export"},
		{RouterAdmin, "GET", "/resources/{id}/audit-events", "/resources/1/audit-events"},
		// Router-admin operational metrics & user management.
		{RouterAdmin, "GET", "/ops/query-evidence-metrics", "/ops/query-evidence-metrics"},
		{RouterAdmin, "GET", "/ops/auth-audit-metrics", "/ops/auth-audit-metrics"},
		{RouterAdmin, "GET", "/ops/workbook-engines", "/ops/workbook-engines"},
		{RouterAdmin, "GET", "/admin/legacy-hash-count", "/admin/legacy-hash-count"},
		{RouterAdmin, "GET", "/admin/users", "/admin/users"},
		{RouterAdmin, "POST", "/admin/users", "/admin/users"},
		{RouterAdmin, "PATCH", "/admin/users/{id}", "/admin/users/7"},
		{RouterAdmin, "POST", "/admin/users/{id}/revoke-sessions", "/admin/users/7/revoke-sessions"},
		{RouterAdmin, "POST", "/admin/users/{id}/reset-mfa", "/admin/users/7/reset-mfa"},
		{RouterAdmin, "GET", "/admin/security-policy", "/admin/security-policy"},
		{RouterAdmin, "PUT", "/admin/security-policy", "/admin/security-policy"},
		{RouterAdmin, "GET", "/admin/teams", "/admin/teams"},
		{RouterAdmin, "POST", "/admin/teams", "/admin/teams"},
		{RouterAdmin, "PATCH", "/admin/teams/{id}", "/admin/teams/1"},
		{RouterAdmin, "DELETE", "/admin/teams/{id}", "/admin/teams/1"},
		{RouterAdmin, "GET", "/admin/teams/{id}/members", "/admin/teams/1/members"},
		{RouterAdmin, "PUT", "/admin/teams/{id}/members/{userId}", "/admin/teams/1/members/7"},
		{RouterAdmin, "DELETE", "/admin/teams/{id}/members/{userId}", "/admin/teams/1/members/7"},
		{RouterAdmin, "PUT", "/admin/teams/{id}/scopes", "/admin/teams/1/scopes"},
		{RouterAdmin, "GET", "/admin/webhooks", "/admin/webhooks"},
		{RouterAdmin, "POST", "/admin/webhooks", "/admin/webhooks"},
		{RouterAdmin, "POST", "/admin/webhooks/rewrap", "/admin/webhooks/rewrap"},
		{RouterAdmin, "PATCH", "/admin/webhooks/{id}", "/admin/webhooks/1"},
		{RouterAdmin, "DELETE", "/admin/webhooks/{id}", "/admin/webhooks/1"},
		{RouterAdmin, "POST", "/admin/webhooks/{id}/test", "/admin/webhooks/1/test"},
		{RouterAdmin, "GET", "/admin/webhooks/{id}/deliveries", "/admin/webhooks/1/deliveries"},
		{RouterAdmin, "POST", "/admin/webhooks/{id}/deliveries/{deliveryId}/replay", "/admin/webhooks/1/deliveries/1/replay"},
		// Router-admin inbound alert integrations (operator session only).
		{RouterAdmin, "GET", "/admin/alert-integrations", "/admin/alert-integrations"},
		{RouterAdmin, "POST", "/admin/alert-integrations", "/admin/alert-integrations"},
		{RouterAdmin, "PATCH", "/admin/alert-integrations/{id}", "/admin/alert-integrations/1"},
		{RouterAdmin, "DELETE", "/admin/alert-integrations/{id}", "/admin/alert-integrations/1"},
		{RouterAdmin, "POST", "/admin/alert-integrations/{id}/rotate-secret", "/admin/alert-integrations/1/rotate-secret"},
		// Router-admin IM interactive approval callback configs & identity bindings (operator session only).
		{RouterAdmin, "GET", "/admin/im-callbacks", "/admin/im-callbacks"},
		{RouterAdmin, "POST", "/admin/im-callbacks", "/admin/im-callbacks"},
		{RouterAdmin, "POST", "/admin/im-callbacks/rewrap", "/admin/im-callbacks/rewrap"},
		{RouterAdmin, "GET", "/admin/im-callbacks/{id}", "/admin/im-callbacks/1"},
		{RouterAdmin, "PATCH", "/admin/im-callbacks/{id}", "/admin/im-callbacks/1"},
		{RouterAdmin, "DELETE", "/admin/im-callbacks/{id}", "/admin/im-callbacks/1"},
		{RouterAdmin, "GET", "/admin/im-identities", "/admin/im-identities"},
		{RouterAdmin, "POST", "/admin/im-identities", "/admin/im-identities"},
		{RouterAdmin, "DELETE", "/admin/im-identities/{id}", "/admin/im-identities/1"},
		// Router-admin CI/CD webhook integrations (operator session only).
		{RouterAdmin, "GET", "/admin/ci-integrations", "/admin/ci-integrations"},
		{RouterAdmin, "POST", "/admin/ci-integrations", "/admin/ci-integrations"},
		{RouterAdmin, "POST", "/admin/ci-integrations/rewrap", "/admin/ci-integrations/rewrap"},
		{RouterAdmin, "GET", "/admin/ci-integrations/{id}", "/admin/ci-integrations/1"},
		{RouterAdmin, "PATCH", "/admin/ci-integrations/{id}", "/admin/ci-integrations/1"},
		{RouterAdmin, "DELETE", "/admin/ci-integrations/{id}", "/admin/ci-integrations/1"},
		// Router-admin External KMS security & SOC2/ISO27001 Compliance Audit Center (fresh global admin operator session only).
		{RouterAdmin, "GET", "/admin/security/kms-status", "/admin/security/kms-status"},
		{RouterAdmin, "POST", "/admin/security/kms-test", "/admin/security/kms-test"},
		{RouterAdmin, "POST", "/admin/security/vault/rewrap", "/admin/security/vault/rewrap"},
		{RouterAdmin, "GET", "/admin/compliance/posture", "/admin/compliance/posture"},
		{RouterAdmin, "GET", "/admin/compliance/evidence-packs", "/admin/compliance/evidence-packs"},
		{RouterAdmin, "POST", "/admin/compliance/evidence-packs", "/admin/compliance/evidence-packs"},
		// Scoped incident command & alert silences (operator session only; viewer read-only).
		{AuthenticatedRead, "GET", "/alert-silences", "/alert-silences"},
		{FreshAnyRole, "POST", "/alert-silences", "/alert-silences"},
		{FreshAnyRole, "DELETE", "/alert-silences/{id}", "/alert-silences/1"},
		{AuthenticatedRead, "GET", "/incidents", "/incidents"},
		{FreshAnyRole, "POST", "/incidents", "/incidents"},
		{AuthenticatedRead, "GET", "/incidents/{id}", "/incidents/1"},
		{FreshAnyRole, "GET", "/incidents/{id}/forensics", "/incidents/1/forensics"},
		{FreshAnyRole, "POST", "/incidents/{id}/forensics/capture", "/incidents/1/forensics/capture"},
		{FreshAnyRole, "POST", "/incidents/{id}/acknowledge", "/incidents/1/acknowledge"},
		{FreshAnyRole, "POST", "/incidents/{id}/mitigate", "/incidents/1/mitigate"},
		{FreshAnyRole, "POST", "/incidents/{id}/resolve", "/incidents/1/resolve"},
		{FreshAnyRole, "POST", "/incidents/{id}/reopen", "/incidents/1/reopen"},
		{FreshAnyRole, "POST", "/incidents/{id}/notes", "/incidents/1/notes"},
		{FreshAnyRole, "PUT", "/incidents/{id}/postmortem", "/incidents/1/postmortem"},
		{AuthenticatedRead, "GET", "/incidents/{id}/postmortem-draft", "/incidents/1/postmortem-draft"},
		{FreshAnyRole, "PUT", "/incidents/{id}/postmortem-draft", "/incidents/1/postmortem-draft"},
		{FreshAnyRole, "DELETE", "/incidents/{id}/postmortem-draft", "/incidents/1/postmortem-draft"},
		{FreshAnyRole, "POST", "/incidents/{id}/postmortem-draft/promote", "/incidents/1/postmortem-draft/promote"},
		{FreshAnyRole, "POST", "/incidents/{id}/link-investigation", "/incidents/1/link-investigation"},
		// Scoped on-call schedules & multi-tier escalation policies (operator session only; viewer read-only).
		{AuthenticatedRead, "GET", "/oncall/schedules", "/oncall/schedules"},
		{FreshAnyRole, "POST", "/oncall/schedules", "/oncall/schedules"},
		{AuthenticatedRead, "GET", "/oncall/schedules/{id}", "/oncall/schedules/1"},
		{FreshAnyRole, "PATCH", "/oncall/schedules/{id}", "/oncall/schedules/1"},
		{FreshAnyRole, "DELETE", "/oncall/schedules/{id}", "/oncall/schedules/1"},
		{AuthenticatedRead, "GET", "/oncall/schedules/{id}/current", "/oncall/schedules/1/current"},
		{AuthenticatedRead, "GET", "/oncall/schedules/{id}/timeline", "/oncall/schedules/1/timeline"},
		{FreshAnyRole, "POST", "/oncall/schedules/{id}/overrides", "/oncall/schedules/1/overrides"},
		{FreshAnyRole, "DELETE", "/oncall/schedules/{id}/overrides/{overrideId}", "/oncall/schedules/1/overrides/1"},
		{AuthenticatedRead, "GET", "/escalation-policies", "/escalation-policies"},
		{FreshAnyRole, "POST", "/escalation-policies", "/escalation-policies"},
		{AuthenticatedRead, "GET", "/escalation-policies/{id}", "/escalation-policies/1"},
		{FreshAnyRole, "PATCH", "/escalation-policies/{id}", "/escalation-policies/1"},
		{FreshAnyRole, "DELETE", "/escalation-policies/{id}", "/escalation-policies/1"},
		// Change governance, maintenance/freeze windows, and governed runbooks (operator session only; viewer read-only).
		{AuthenticatedRead, "GET", "/governance-windows", "/governance-windows"},
		{FreshAnyRole, "POST", "/governance-windows", "/governance-windows"},
		{AuthenticatedRead, "GET", "/governance-windows/{id}", "/governance-windows/1"},
		{FreshAnyRole, "POST", "/governance-windows/{id}/cancel", "/governance-windows/1/cancel"},
		{AuthenticatedRead, "GET", "/changes", "/changes"},
		{FreshAnyRole, "POST", "/changes", "/changes"},
		{AuthenticatedRead, "GET", "/changes/{id}", "/changes/1"},
		{FreshAnyRole, "PATCH", "/changes/{id}", "/changes/1"},
		{FreshAnyRole, "POST", "/changes/{id}/submit", "/changes/1/submit"},
		{FreshAnyRole, "POST", "/changes/{id}/withdraw", "/changes/1/withdraw"},
		{FreshAnyRole, "POST", "/changes/{id}/approve", "/changes/1/approve"},
		{FreshAnyRole, "POST", "/changes/{id}/reject", "/changes/1/reject"},
		{FreshAnyRole, "POST", "/changes/{id}/start", "/changes/1/start"},
		{FreshAnyRole, "POST", "/changes/{id}/complete", "/changes/1/complete"},
		{FreshAnyRole, "POST", "/changes/{id}/cancel", "/changes/1/cancel"},
		// Phase 3 (v1.23.0): 3-Second Change Pre-Flight & Configurable Multi-Stage Approval Workflows.
		{AuthenticatedRead, "GET", "/changes/{id}/preflight", "/changes/1/preflight"},
		{FreshAnyRole, "POST", "/changes/{id}/preflight", "/changes/1/preflight"},
		{AuthenticatedRead, "GET", "/changes/{id}/preflight/history", "/changes/1/preflight/history"},
		{FreshAnyRole, "GET", "/sql-rollouts/{id}/stages/{stageOrdinal}/preflight", "/sql-rollouts/1/stages/1/preflight"},
		{RouterAdmin, "GET", "/admin/approval-workflows", "/admin/approval-workflows"},
		{RouterAdmin, "POST", "/admin/approval-workflows", "/admin/approval-workflows"},
		{RouterAdmin, "PUT", "/admin/approval-workflows/{id}", "/admin/approval-workflows/1"},
		{RouterAdmin, "DELETE", "/admin/approval-workflows/{id}", "/admin/approval-workflows/1"},
		{RouterAdmin, "GET", "/admin/runbook-targets", "/admin/runbook-targets"},
		{RouterAdmin, "POST", "/admin/runbook-targets", "/admin/runbook-targets"},
		{RouterAdmin, "POST", "/admin/runbook-targets/rewrap", "/admin/runbook-targets/rewrap"},
		{RouterAdmin, "GET", "/admin/runbook-targets/{id}", "/admin/runbook-targets/1"},
		{RouterAdmin, "PATCH", "/admin/runbook-targets/{id}", "/admin/runbook-targets/1"},
		{RouterAdmin, "DELETE", "/admin/runbook-targets/{id}", "/admin/runbook-targets/1"},
		{AuthenticatedRead, "GET", "/runbooks", "/runbooks"},
		{FreshAnyRole, "POST", "/runbooks", "/runbooks"},
		{AuthenticatedRead, "GET", "/runbooks/{id}", "/runbooks/1"},
		{FreshAnyRole, "POST", "/runbooks/{id}/versions", "/runbooks/1/versions"},
		{FreshAnyRole, "POST", "/runbooks/{id}/publish", "/runbooks/1/publish"},
		{FreshAnyRole, "POST", "/runbooks/{id}/archive", "/runbooks/1/archive"},
		{AuthenticatedRead, "POST", "/runbooks/{id}/dry-run", "/runbooks/1/dry-run"},
		{FreshAnyRole, "POST", "/runbooks/{id}/executions", "/runbooks/1/executions"},
		{AuthenticatedRead, "GET", "/runbook-executions", "/runbook-executions"},
		{AuthenticatedRead, "GET", "/runbook-executions/{id}", "/runbook-executions/1"},
		{FreshAnyRole, "POST", "/runbook-executions/{id}/approve", "/runbook-executions/1/approve"},
		{FreshAnyRole, "POST", "/runbook-executions/{id}/reject", "/runbook-executions/1/reject"},
		{FreshAnyRole, "POST", "/runbook-executions/{id}/execute", "/runbook-executions/1/execute"},
		{FreshAnyRole, "POST", "/runbook-executions/{id}/cancel", "/runbook-executions/1/cancel"},
		// Discovery runs & Company SRE Operations Dashboard (operator session only; live AccessScope enforced).
		{AuthenticatedRead, "GET", "/ops/discovery-runs", "/ops/discovery-runs"},
		{AuthenticatedRead, "GET", "/ops/metrics/sre", "/ops/metrics/sre"},
		{AuthenticatedRead, "GET", "/ops/metrics/sre/trends", "/ops/metrics/sre/trends"},
		// Service SLOs & Error Budgets (read-only personal ops:read; mutations strictly human non-viewer).
		{AuthenticatedRead, "GET", "/ops/slos", "/ops/slos"},
		{FreshAnyRole, "POST", "/ops/slos", "/ops/slos"},
		{AuthenticatedRead, "GET", "/ops/slos/{id}", "/ops/slos/1"},
		{FreshAnyRole, "PATCH", "/ops/slos/{id}", "/ops/slos/1"},
		{FreshAnyRole, "DELETE", "/ops/slos/{id}", "/ops/slos/1"},
		// Phase 2 (v1.6.0 Wave 1): Built-in HA Scheduler & Unified Expiry Radar (operator session only; viewer read-only).
		{AuthenticatedRead, "GET", "/ops/schedules", "/ops/schedules"},
		{FreshAnyRole, "POST", "/ops/schedules", "/ops/schedules"},
		{AuthenticatedRead, "GET", "/ops/schedules/{id}", "/ops/schedules/1"},
		{FreshAnyRole, "PATCH", "/ops/schedules/{id}", "/ops/schedules/1"},
		{FreshAnyRole, "DELETE", "/ops/schedules/{id}", "/ops/schedules/1"},
		{AuthenticatedRead, "GET", "/ops/schedules/{id}/runs", "/ops/schedules/1/runs"},
		{FreshAnyRole, "POST", "/ops/schedules/{id}/trigger", "/ops/schedules/1/trigger"},
		{AuthenticatedRead, "GET", "/ops/expiry-radar", "/ops/expiry-radar"},
		{AuthenticatedRead, "GET", "/ops/db-health-digest/preview", "/ops/db-health-digest/preview"},
		// Phase 2 (v1.6.0 Wave 2): Authenticated Zero-Trust Company Status Page & Curated Stakeholder Updates.
		{AuthenticatedRead, "GET", "/status/overview", "/status/overview"},
		{AuthenticatedRead, "GET", "/incidents/{id}/status-updates", "/incidents/1/status-updates"},
		{FreshAnyRole, "POST", "/incidents/{id}/status-updates", "/incidents/1/status-updates"},
		{FreshAnyRole, "PATCH", "/incidents/{id}/status-updates/{updateId}", "/incidents/1/status-updates/1"},
		{RouterAdmin, "GET", "/admin/status-page/components", "/admin/status-page/components"},
		{RouterAdmin, "POST", "/admin/status-page/components", "/admin/status-page/components"},
		{RouterAdmin, "PATCH", "/admin/status-page/components/{id}", "/admin/status-page/components/1"},
		{RouterAdmin, "DELETE", "/admin/status-page/components/{id}", "/admin/status-page/components/1"},
		// Phase 3 (v1.7.0 Wave 1): SQL Change Lint, Read-Only Impact Precheck & Governed Team SQL Snippet Library (operator session only; viewer read-only).
		{FreshAnyRole, "POST", "/changes/sql-lint", "/changes/sql-lint"},
		{AuthenticatedRead, "GET", "/changes/{id}/sql-prechecks", "/changes/1/sql-prechecks"},
		{FreshAnyRole, "POST", "/changes/{id}/sql-prechecks", "/changes/1/sql-prechecks"},
		{AuthenticatedRead, "GET", "/changes/{id}/sql-prechecks/{precheckId}", "/changes/1/sql-prechecks/1"},
		{AuthenticatedRead, "GET", "/query/team-snippets", "/query/team-snippets"},
		{FreshAnyRole, "POST", "/query/team-snippets", "/query/team-snippets"},
		{AuthenticatedRead, "GET", "/query/team-snippets/{id}", "/query/team-snippets/1"},
		{FreshAnyRole, "PATCH", "/query/team-snippets/{id}", "/query/team-snippets/1"},
		{FreshAnyRole, "DELETE", "/query/team-snippets/{id}", "/query/team-snippets/1"},
		// Phase 4 (v1.8.0 Wave 1): Database Diagnostics & Remediation Foundation (operator session only).
		{RouterAdmin, "GET", "/admin/db-diagnostic-credentials", "/admin/db-diagnostic-credentials"},
		{RouterAdmin, "POST", "/admin/db-diagnostic-credentials", "/admin/db-diagnostic-credentials"},
		{RouterAdmin, "PUT", "/admin/db-diagnostic-credentials/{id}", "/admin/db-diagnostic-credentials/1"},
		{RouterAdmin, "DELETE", "/admin/db-diagnostic-credentials/{id}", "/admin/db-diagnostic-credentials/1"},
		{RouterAdmin, "POST", "/admin/db-diagnostic-credentials/{id}/test", "/admin/db-diagnostic-credentials/1/test"},
		{RouterAdmin, "GET", "/admin/db-diagnostic-targets", "/admin/db-diagnostic-targets"},
		{RouterAdmin, "POST", "/admin/db-diagnostic-targets", "/admin/db-diagnostic-targets"},
		{RouterAdmin, "PUT", "/admin/db-diagnostic-targets/{id}", "/admin/db-diagnostic-targets/1"},
		{RouterAdmin, "DELETE", "/admin/db-diagnostic-targets/{id}", "/admin/db-diagnostic-targets/1"},
		{RouterAdmin, "GET", "/admin/db-health-scoring-policies", "/admin/db-health-scoring-policies"},
		{RouterAdmin, "PUT", "/admin/db-health-scoring-policies/{scopeKey}", "/admin/db-health-scoring-policies/engine:mysql"},
		{RouterAdmin, "DELETE", "/admin/db-health-scoring-policies/{scopeKey}", "/admin/db-health-scoring-policies/engine:mysql"},
		{FreshAnyRole, "GET", "/databases/health-summary", "/databases/health-summary"},
		{FreshAnyRole, "GET", "/databases/{id}/health-profile", "/databases/22/health-profile"},
		{FreshAnyRole, "GET", "/databases/{id}/tables/lifecycle", "/databases/22/tables/lifecycle?table=orders"},
		{FreshAnyRole, "GET", "/databases/{id}/diagnostics/overview", "/databases/22/diagnostics/overview"},
		{FreshAnyRole, "GET", "/databases/{id}/diagnostics/history", "/databases/22/diagnostics/history"},
		{FreshAnyRole, "GET", "/databases/{id}/workload", "/databases/22/workload"},
		{FreshAnyRole, "GET", "/databases/{id}/slow-queries/top", "/databases/22/slow-queries/top"},
		{FreshAnyRole, "GET", "/databases/{id}/slow-queries/trends", "/databases/22/slow-queries/trends"},
		{FreshAnyRole, "POST", "/databases/{id}/slow-queries/draft-index-change", "/databases/22/slow-queries/draft-index-change"},
		{FreshAnyRole, "GET", "/databases/{id}/pg-maintenance-advisor", "/databases/22/pg-maintenance-advisor"},
		{FreshAnyRole, "GET", "/databases/{id}/remediations", "/databases/22/remediations"},
		{FreshAnyRole, "POST", "/databases/{id}/remediations", "/databases/22/remediations"},
		// Phase 4 (v1.24.0): Cluster-wide maintenance lock, throttled archive estimate & gh-ost orphan scan.
		{FreshAnyRole, "GET", "/databases/{id}/maintenance-lock", "/databases/22/maintenance-lock"},
		{FreshNonViewer, "POST", "/databases/{id}/maintenance/archive-estimate", "/databases/22/maintenance/archive-estimate"},
		{FreshAnyRole, "GET", "/databases/{id}/maintenance/ghost-orphans", "/databases/22/maintenance/ghost-orphans"},
		// Phase 5 (v1.9.0 Wave 1): Controlled SQL Change Execution Engine Foundation (operator session only).
		{FreshAnyRole, "GET", "/db-execution-credentials", "/db-execution-credentials"},
		{RouterAdmin, "GET", "/admin/db-execution-credentials", "/admin/db-execution-credentials"},
		{RouterAdmin, "POST", "/admin/db-execution-credentials", "/admin/db-execution-credentials"},
		{RouterAdmin, "PUT", "/admin/db-execution-credentials/{id}", "/admin/db-execution-credentials/1"},
		{RouterAdmin, "DELETE", "/admin/db-execution-credentials/{id}", "/admin/db-execution-credentials/1"},
		{RouterAdmin, "POST", "/admin/db-execution-credentials/{id}/test", "/admin/db-execution-credentials/1/test"},
		{RouterAdmin, "GET", "/admin/db-ddl-runners", "/admin/db-ddl-runners"},
		{RouterAdmin, "POST", "/admin/db-ddl-runners", "/admin/db-ddl-runners"},
		{RouterAdmin, "PUT", "/admin/db-ddl-runners/{id}", "/admin/db-ddl-runners/1"},
		{RouterAdmin, "POST", "/admin/db-ddl-runners/{id}/rotate-token", "/admin/db-ddl-runners/1/rotate-token"},
		{RouterAdmin, "DELETE", "/admin/db-ddl-runners/{id}", "/admin/db-ddl-runners/1"},
		{AuthenticatedRead, "GET", "/changes/{id}/execution-plans", "/changes/1/execution-plans"},
		{FreshAnyRole, "POST", "/changes/{id}/execution-plans", "/changes/1/execution-plans"},
		{AuthenticatedRead, "GET", "/changes/{id}/execution", "/changes/1/execution"},
		{FreshAnyRole, "POST", "/changes/{id}/execution", "/changes/1/execution"},
		{FreshAnyRole, "POST", "/changes/{id}/execution/schedule", "/changes/1/execution/schedule"},
		{FreshAnyRole, "POST", "/changes/{id}/execution/schedule/cancel", "/changes/1/execution/schedule/cancel"},
		{FreshAnyRole, "POST", "/changes/{id}/execution/control", "/changes/1/execution/control"},
		{FreshAnyRole, "POST", "/changes/{id}/execution/cut-over", "/changes/1/execution/cut-over"},
		{FreshAnyRole, "POST", "/changes/{id}/execution/flashback-plan", "/changes/1/execution/flashback-plan"},
		{FreshAnyRole, "POST", "/changes/{id}/execution/rollback", "/changes/1/execution/rollback"},
		{RouterAdmin, "POST", "/changes/{id}/execution/reconcile", "/changes/1/execution/reconcile"},
		{RouterAdmin, "GET", "/admin/query-credential-secrets", "/admin/query-credential-secrets"},
		{RouterAdmin, "POST", "/admin/query-credential-secrets/rewrap", "/admin/query-credential-secrets/rewrap"},
		{RouterAdmin, "PUT", "/admin/query-credential-secrets/{credentialRef}", "/admin/query-credential-secrets/ORDER_MYSQL_RO"},
		{RouterAdmin, "DELETE", "/admin/query-credential-secrets/{credentialRef}", "/admin/query-credential-secrets/ORDER_MYSQL_RO"},
		{RouterAdmin, "GET", "/admin/workbook-engines", "/admin/workbook-engines"},
		{RouterAdmin, "GET", "/admin/workbook-engines/{resourceId}", "/admin/workbook-engines/22"},
		{RouterAdmin, "PUT", "/admin/workbook-engines/{resourceId}", "/admin/workbook-engines/22"},
		{RouterAdmin, "DELETE", "/admin/workbook-engines/{resourceId}", "/admin/workbook-engines/22"},
		{RouterAdmin, "GET", "/admin/onboarding/summary", "/admin/onboarding/summary"},
		// Investigation reads and personal draft creation (fresh human session or personal token);
		// rerun mutations remain operator session only.
		{FreshAnyRole, "GET", "/resources/{id}/deployment-investigation", "/resources/1/deployment-investigation"},
		{FreshAnyRole, "GET", "/resources/{id}/service-investigation", "/resources/5/service-investigation"},
		{FreshAnyRole, "POST", "/resources/{id}/investigations", "/resources/5/investigations"},
		{FreshAnyRole, "GET", "/me/investigations", "/me/investigations"},
		{FreshAnyRole, "GET", "/me/investigations/{runId}", "/me/investigations/1"},
		{FreshAnyRole, "POST", "/me/investigations/{runId}/rerun", "/me/investigations/1/rerun"},
		{FreshAnyRole, "GET", "/investigations", "/investigations"},
		{FreshAnyRole, "GET", "/investigations/{runId}", "/investigations/1"},
		{FreshAnyRole, "POST", "/investigations/{runId}/rerun", "/investigations/1/rerun"},
		// Fresh-any-role query surfaces.
		{FreshAnyRole, "GET", "/query-executions/active", "/query-executions/active"},
		{FreshAnyRole, "POST", "/query-executions/active/{activeId}/kill", "/query-executions/active/aq_0123456789abcdef0123456789abcdef/kill"},
		{FreshAnyRole, "POST", "/query-access-requests", "/query-access-requests"},
		{FreshAnyRole, "GET", "/query-access-requests", "/query-access-requests"},
		{FreshAnyRole, "GET", "/query-access-requests/{id}", "/query-access-requests/1"},
		{FreshAnyRole, "POST", "/query-access-requests/{id}/cancel", "/query-access-requests/1/cancel"},
		{ConditionalApprovalDecision, "POST", "/query-access-requests/{id}/approve", "/query-access-requests/1/approve"},
		{ConditionalApprovalDecision, "POST", "/query-access-requests/{id}/reject", "/query-access-requests/1/reject"},
		{RouterAdmin, "POST", "/query-access-requests/{id}/revoke", "/query-access-requests/1/revoke"},
		{FreshAnyRole, "POST", "/query-targets/{id}/execute", "/query-targets/22/execute"},
		{FreshAnyRole, "POST", "/query-targets/{id}/explain", "/query-targets/22/explain"},
		{FreshAnyRole, "POST", "/query-targets/{id}/related-records", "/query-targets/22/related-records"},
		{FreshAnyRole, "GET", "/query-targets/{id}/executions", "/query-targets/22/executions"},
		{FreshTargetApproval, "GET", "/query-targets/{id}/redis/keys", "/query-targets/22/redis/keys?pattern=order%3A%2A"},
		{FreshTargetApproval, "GET", "/query-targets/{id}/mongo/collections", "/query-targets/22/mongo/collections"},
		{FreshTargetApproval, "GET", "/query-targets/{id}/clickhouse/schema", "/query-targets/22/clickhouse/schema"},
		{FreshTargetApproval, "GET", "/query-targets/{id}/clickhouse/partitions", "/query-targets/22/clickhouse/partitions?table=events"},
		{FreshAnyRole, "GET", "/query-schema-search", "/query-schema-search?q=order_id"},
		{FreshAnyRole, "GET", "/query-targets/{id}/schema/databases", "/query-targets/22/schema/databases"},
		{FreshAnyRole, "GET", "/query-targets/{id}/schema/schemas", "/query-targets/22/schema/schemas?database=orders"},
		{FreshAnyRole, "GET", "/query-targets/{id}/schema/objects", "/query-targets/22/schema/objects?database=orders"},
		{FreshAnyRole, "GET", "/query-targets/{id}/schema/object-details", "/query-targets/22/schema/object-details?database=orders&name=users&kind=table"},
		{FreshAnyRole, "GET", "/query-targets/{id}/schema/table-definition", "/query-targets/22/schema/table-definition?database=orders&name=users"},
		{FreshAnyRole, "GET", "/query-targets/{id}/schema/relationship-map", "/query-targets/22/schema/relationship-map?database=orders&name=users"},
		{FreshAnyRole, "GET", "/query-targets/credentials", "/query-targets/credentials?targetId=22"},
		{FreshAnyRole, "GET", "/query-targets/{id}/credential", "/query-targets/22/credential"},
		{FreshAnyRole, "GET", "/query-targets/{id}/saved-statements", "/query-targets/22/saved-statements"},
		{FreshAnyRole, "POST", "/query-targets/{id}/saved-statements/{statementId}/execute", "/query-targets/22/saved-statements/1/execute"},
		// Handler-admin credential writes (router also requires admin).
		{RouterAdmin, "POST", "/query-targets/{id}/credential/test", "/query-targets/22/credential/test"},
		{HandlerAdmin, "PUT", "/query-targets/{id}/credential", "/query-targets/22/credential"},
		{HandlerAdmin, "DELETE", "/query-targets/{id}/credential", "/query-targets/22/credential"},
		// Handler-admin disclosure operations, including GET.
		{RouterAdmin, "GET", "/query-targets/{id}/disclosure-catalog", "/query-targets/22/disclosure-catalog"},
		{HandlerAdmin, "GET", "/query-disclosure-policies", "/query-disclosure-policies?targetResourceId=22"},
		{HandlerAdmin, "POST", "/query-disclosure-policies", "/query-disclosure-policies"},
		{HandlerAdmin, "PUT", "/query-disclosure-policies", "/query-disclosure-policies"},
		{RouterAdmin, "PUT", "/query-disclosure-policies/bulk", "/query-disclosure-policies/bulk"},
		{HandlerAdmin, "DELETE", "/query-disclosure-policies", "/query-disclosure-policies?targetResourceId=22&databaseName=orders&objectName=users&columnName=email"},
		// Phase 6 (v1.10.0 Wave 1): Cross-Target Schema Diff & Tightening-Only Disclosure Auto-Discovery (operator session only).
		{FreshAnyRole, "POST", "/query/schema-diff", "/query/schema-diff"},
		{FreshAnyRole, "POST", "/query/schema-diff/create-change", "/query/schema-diff/create-change"},
		{RouterAdmin, "POST", "/admin/query-disclosure-policies/discover", "/admin/query-disclosure-policies/discover"},
		{RouterAdmin, "POST", "/admin/query-disclosure-policies/apply-suggestions", "/admin/query-disclosure-policies/apply-suggestions"},
		// Phase 6 (v1.10.0 Wave 2): GitOps SQL PR Intake/Adoption & Multi-Stage Progressive SQL Rollout Pipelines (operator session only).
		{RouterAdmin, "GET", "/admin/gitops-sql-integrations", "/admin/gitops-sql-integrations"},
		{RouterAdmin, "POST", "/admin/gitops-sql-integrations", "/admin/gitops-sql-integrations"},
		{RouterAdmin, "POST", "/admin/gitops-sql/rewrap", "/admin/gitops-sql/rewrap"},
		{RouterAdmin, "PATCH", "/admin/gitops-sql-integrations/{id}", "/admin/gitops-sql-integrations/1"},
		{RouterAdmin, "POST", "/admin/gitops-sql-integrations/{id}/rotate-secret", "/admin/gitops-sql-integrations/1/rotate-secret"},
		{RouterAdmin, "DELETE", "/admin/gitops-sql-integrations/{id}", "/admin/gitops-sql-integrations/1"},
		{AuthenticatedRead, "GET", "/gitops-sql-revisions", "/gitops-sql-revisions"},
		{AuthenticatedRead, "GET", "/gitops-sql-revisions/{id}", "/gitops-sql-revisions/1"},
		{FreshAnyRole, "POST", "/gitops-sql-revisions/{id}/adopt", "/gitops-sql-revisions/1/adopt"},
		{FreshAnyRole, "POST", "/gitops-sql-revisions/{id}/reject", "/gitops-sql-revisions/1/reject"},
		{AuthenticatedRead, "GET", "/sql-rollout-pipelines", "/sql-rollout-pipelines"},
		{AuthenticatedRead, "GET", "/sql-rollout-pipelines/{id}", "/sql-rollout-pipelines/1"},
		{FreshAnyRole, "POST", "/sql-rollout-pipelines", "/sql-rollout-pipelines"},
		{FreshAnyRole, "PUT", "/sql-rollout-pipelines/{id}", "/sql-rollout-pipelines/1"},
		{FreshAnyRole, "DELETE", "/sql-rollout-pipelines/{id}", "/sql-rollout-pipelines/1"},
		{AuthenticatedRead, "GET", "/sql-rollouts", "/sql-rollouts"},
		{AuthenticatedRead, "GET", "/sql-rollouts/{id}", "/sql-rollouts/1"},
		{FreshAnyRole, "POST", "/sql-rollouts", "/sql-rollouts"},
		{FreshAnyRole, "POST", "/sql-rollouts/{id}/stages/{stageOrdinal}/compile", "/sql-rollouts/1/stages/1/compile"},
		{FreshAnyRole, "POST", "/sql-rollouts/{id}/stages/{stageOrdinal}/submit", "/sql-rollouts/1/stages/1/submit"},
		{FreshAnyRole, "POST", "/sql-rollouts/{id}/stages/{stageOrdinal}/approve", "/sql-rollouts/1/stages/1/approve"},
		{FreshAnyRole, "POST", "/sql-rollouts/{id}/stages/{stageOrdinal}/execute", "/sql-rollouts/1/stages/1/execute"},
		{FreshAnyRole, "POST", "/sql-rollouts/{id}/pause", "/sql-rollouts/1/pause"},
		{FreshAnyRole, "POST", "/sql-rollouts/{id}/resume", "/sql-rollouts/1/resume"},
		{FreshAnyRole, "POST", "/sql-rollouts/{id}/cancel", "/sql-rollouts/1/cancel"},
		// Phase 6 (v1.10.0 Wave 3): Agent-Ready Governed MCP surfaces (human operator sessions + gated personal tokens).
		{AuthenticatedRead, "GET", "/mcp/capabilities", "/mcp/capabilities"},
		{FreshAnyRole, "POST", "/changes/sql-draft", "/changes/sql-draft"},
		{AuthenticatedRead, "GET", "/query/disclosure-explain", "/query/disclosure-explain?targetResourceId=22&databaseName=orders&tableName=users"},
		// Phase 6 (v1.12.0): Governed Asynchronous Data Export Tickets (fresh human operator sessions only; zero machine credentials).
		{FreshAnyRole, "GET", "/data-exports", "/data-exports"},
		{FreshAnyRole, "POST", "/data-exports", "/data-exports"},
		{FreshAnyRole, "GET", "/data-exports/{id}", "/data-exports/1"},
		{ConditionalApprovalDecision, "POST", "/data-exports/{id}/approve", "/data-exports/1/approve"},
		{ConditionalApprovalDecision, "POST", "/data-exports/{id}/reject", "/data-exports/1/reject"},
		{FreshAnyRole, "POST", "/data-exports/{id}/cancel", "/data-exports/1/cancel"},
		{FreshAnyRole, "POST", "/data-exports/{id}/revoke", "/data-exports/1/revoke"},
		{FreshAnyRole, "GET", "/data-exports/{id}/download", "/data-exports/1/download"},
		// Phase 6 (v1.13.0): Team online presence, Agent Bridge installer metadata, and optional stateless AI chat proxy (human operator sessions only).
		{FreshAnyRole, "POST", "/presence/heartbeat", "/presence/heartbeat"},
		{FreshAnyRole, "GET", "/presence", "/presence"},
		{FreshAnyRole, "GET", "/agent-bridge/install-info", "/agent-bridge/install-info"},
		{FreshAnyRole, "POST", "/ai-assistant/proxy/chat", "/ai-assistant/proxy/chat"},
		// Phase 6 (v1.14.0): Configurable Per-Environment SQL Audit Rule Engine (human operator sessions only).
		{AuthenticatedRead, "GET", "/sql-audit-rules", "/sql-audit-rules"},
		{RouterAdmin, "PUT", "/admin/sql-audit-rules", "/admin/sql-audit-rules"},
		{RouterAdmin, "POST", "/admin/sql-audit-rules/reset", "/admin/sql-audit-rules/reset"},
		// Phase 6 (v1.15.0): Global Data Dictionary, Business Notes, Favorite Tables & Database-Wide ER Diagram (human operator sessions only).
		{FreshAnyRole, "GET", "/schema-catalog/search", "/schema-catalog/search?q=order_id"},
		{AuthenticatedRead, "GET", "/schema-catalog/notes", "/schema-catalog/notes"},
		{FreshAnyRole, "PUT", "/schema-catalog/notes", "/schema-catalog/notes"},
		{FreshAnyRole, "DELETE", "/schema-catalog/notes/{id}", "/schema-catalog/notes/1"},
		{AuthenticatedRead, "GET", "/me/favorite-tables", "/me/favorite-tables"},
		{FreshAnyRole, "PUT", "/me/favorite-tables", "/me/favorite-tables"},
		{FreshAnyRole, "DELETE", "/me/favorite-tables", "/me/favorite-tables?resourceId=22&database=orders&table=users"},
		{FreshAnyRole, "GET", "/query-targets/{id}/er-graph", "/query-targets/22/er-graph?database=orders"},
		// Conditional saved-statement mutations (38R, service-level scope/owner policy).
		{ConditionalSavedStatementMutation, "POST", "/query-targets/{id}/saved-statements", "/query-targets/22/saved-statements"},
		{ConditionalSavedStatementMutation, "PUT", "/query-targets/{id}/saved-statements/{statementId}", "/query-targets/22/saved-statements/1"},
		{ConditionalSavedStatementMutation, "DELETE", "/query-targets/{id}/saved-statements/{statementId}", "/query-targets/22/saved-statements/1"},
	}
}
