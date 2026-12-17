package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// registerPhase3Routes mounts v1.7.0 Phase 3 routes (Change Request SQL
// Prechecks & Governed Team SQL Snippet Library) strictly behind Operator
// Session authentication (ADR-4, ADR-5; 403 machine_scope_denied for chmp_*).
func registerPhase3Routes(
	router *chi.Mux,
	deps Dependencies,
	requireUser func(http.Handler) http.Handler,
	emitter service.AuthAuditEmitter,
) {
	fresh := requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter)

	if deps.SQLPrecheckService != nil {
		sqlDraftPersonalOrHuman := requireUserOrPersonalCredential(deps.MachineCredentialService, model.MachineScopeSQLChangeDraft, fresh)
		router.With(requireUser).Get("/changes/{id}/sql-prechecks", handleListChangeSQLPrechecks(deps.SQLPrecheckService))
		router.With(requireUser).Get("/changes/{id}/sql-prechecks/{precheckId}", handleGetChangeSQLPrecheck(deps.SQLPrecheckService))
		router.With(observePersonalMCPAction(deps.MetricsRegistry, "sql_lint"), sqlDraftPersonalOrHuman, requireNonViewerActor(emitter)).
			Post("/changes/sql-lint", handleSQLLintPreview(deps.SQLPrecheckService, deps.PersonalQueryBudget))
		router.With(observePersonalMCPAction(deps.MetricsRegistry, "sql_precheck"), sqlDraftPersonalOrHuman, requireNonViewerActor(emitter)).
			Post("/changes/{id}/sql-prechecks", handleAttachChangeSQLPrecheck(deps.SQLPrecheckService, deps.PersonalQueryBudget))
	}

	if deps.SQLAuditRuleService != nil {
		router.With(requireUser).Get("/sql-audit-rules", handleGetSQLAuditRules(deps.SQLAuditRuleService))
		router.Group(func(r chi.Router) {
			r.Use(fresh)
			r.Use(requireAdminActor(emitter))
			r.Put("/admin/sql-audit-rules", handleUpdateSQLAuditRules(deps.SQLAuditRuleService))
			r.Post("/admin/sql-audit-rules/reset", handleResetSQLAuditRules(deps.SQLAuditRuleService))
		})
	}

	if deps.TeamSQLSnippetService != nil {
		router.With(requireUser).Get("/query/team-snippets", handleListTeamSnippets(deps.TeamSQLSnippetService))
		router.With(requireUser).Get("/query/team-snippets/{id}", handleGetTeamSnippet(deps.TeamSQLSnippetService))
		router.Group(func(r chi.Router) {
			r.Use(fresh)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/query/team-snippets", handleCreateTeamSnippet(deps.TeamSQLSnippetService))
			r.Patch("/query/team-snippets/{id}", handleUpdateTeamSnippet(deps.TeamSQLSnippetService))
			r.Delete("/query/team-snippets/{id}", handleDeleteTeamSnippet(deps.TeamSQLSnippetService))
		})
	}
}
