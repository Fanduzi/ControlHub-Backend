package api

import (
	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// registerDBDiagnosticsRoutes mounts v1.8.0 Wave 1 Database Diagnostics routes
// strictly behind fresh Operator Session authentication (zero machine
// credential admission; chmp_* returns 403 machine_scope_denied).
func registerDBDiagnosticsRoutes(
	router *chi.Mux,
	deps Dependencies,
	emitter service.AuthAuditEmitter,
) {
	if deps.DBDiagnosticsService == nil {
		return
	}
	fresh := requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter)

	// Global-admin-only diagnostic credential & target management routes.
	router.Group(func(r chi.Router) {
		r.Use(fresh)
		r.Use(requireAdminActor(emitter))
		r.Get("/admin/db-diagnostic-credentials", handleListDBDiagCredentials(deps.DBDiagnosticsService))
		r.Post("/admin/db-diagnostic-credentials", handleCreateDBDiagCredential(deps.DBDiagnosticsService))
		r.Put("/admin/db-diagnostic-credentials/{id}", handleUpdateDBDiagCredential(deps.DBDiagnosticsService))
		r.Delete("/admin/db-diagnostic-credentials/{id}", handleDeleteDBDiagCredential(deps.DBDiagnosticsService))
		r.Post("/admin/db-diagnostic-credentials/{id}/test", handleTestDBDiagCredential(deps.DBDiagnosticsService))

		r.Get("/admin/db-diagnostic-targets", handleListDBDiagTargets(deps.DBDiagnosticsService))
		r.Post("/admin/db-diagnostic-targets", handleCreateDBDiagTarget(deps.DBDiagnosticsService))
		r.Put("/admin/db-diagnostic-targets/{id}", handleUpdateDBDiagTarget(deps.DBDiagnosticsService))
		r.Delete("/admin/db-diagnostic-targets/{id}", handleDeleteDBDiagTarget(deps.DBDiagnosticsService))

		r.Get("/admin/db-health-scoring-policies", handleListDBHealthScoringPolicies(deps.DBDiagnosticsService))
		r.Put("/admin/db-health-scoring-policies/{scopeKey}", handleUpsertDBHealthScoringPolicy(deps.DBDiagnosticsService))
		r.Delete("/admin/db-health-scoring-policies/{scopeKey}", handleDeleteDBHealthScoringPolicy(deps.DBDiagnosticsService))
	})

	// Operator-session-only live diagnostics reads and controlled remediation
	// (scoped live AccessScope, fail-closed production MFA / step-up TOTP,
	// whole-instance detail redaction for scoped roles).
	router.Group(func(r chi.Router) {
		r.Use(fresh)
		r.Get("/databases/{id}/diagnostics/overview", handleGetDatabaseDiagnosticsOverview(deps.DBDiagnosticsService))
		r.Get("/databases/{id}/diagnostics/history", handleGetDatabaseDiagnosticsHistory(deps.DBDiagnosticsService))
		r.Get("/databases/{id}/slow-queries/top", handleGetDatabaseSlowQueriesTop(deps.DBDiagnosticsService))
		r.Get("/databases/{id}/slow-queries/trends", handleGetDatabaseSlowQueriesTrends(deps.DBDiagnosticsService))
		r.Post("/databases/{id}/slow-queries/draft-index-change", handleCreateDatabaseSlowQueryIndexDraft(deps.DBDiagnosticsService))
		r.Get("/databases/{id}/pg-maintenance-advisor", handleGetDatabasePGMaintenanceAdvisor(deps.DBDiagnosticsService))
		r.Get("/databases/{id}/remediations", handleListDatabaseRemediations(deps.DBDiagnosticsService))
		r.Post("/databases/{id}/remediations", handleCreateDatabaseRemediation(deps.DBDiagnosticsService))
	})

	// Cross-engine table workload attribution, health profiles, fleet health
	// summary, and single-table lifecycle timeline accept fresh Operator Session
	// OR personally owned ops:read Machine Credential (persisted snapshots only on tokens).
	opsRead := requireUserOrPersonalCredential(deps.MachineCredentialService, model.MachineScopeOpsRead, fresh)
	router.With(opsRead).Get("/databases/health-summary", handleGetDatabasesHealthSummary(deps.DBDiagnosticsService, deps.PersonalQueryBudget))
	router.With(opsRead).Get("/databases/{id}/health-profile", handleGetDatabaseHealthProfile(deps.DBDiagnosticsService, deps.PersonalQueryBudget))
	router.With(opsRead).Get("/databases/{id}/tables/lifecycle", handleGetDatabaseTableLifecycle(deps.DBDiagnosticsService, deps.PersonalQueryBudget))
	router.With(opsRead).Get("/databases/{id}/workload", handleGetDatabaseWorkload(deps.DBDiagnosticsService, deps.PersonalQueryBudget))
}
