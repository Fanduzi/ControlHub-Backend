package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/fan/controlhub/internal/service"
)

// registerSQLExecRoutes mounts v1.9.0 Wave 1 Managed SQL Change Execution
// Engine routes strictly behind Operator Session authentication (zero machine
// credential admission; chmp_* returns 403 machine_scope_denied).
func registerSQLExecRoutes(
	router *chi.Mux,
	deps Dependencies,
	requireUser func(http.Handler) http.Handler,
	emitter service.AuthAuditEmitter,
) {
	fresh := requireFreshQueryActor(deps.AuthService, deps.QueryExecutionAuth, emitter)

	if deps.DBExecCredentialService != nil {
		router.Group(func(r chi.Router) {
			r.Use(fresh)
			r.Use(requireNonViewerActor(emitter))
			r.Get("/db-execution-credentials", handleListScopedDBExecCredentials(deps.DBExecCredentialService))
		})
		router.Group(func(r chi.Router) {
			r.Use(fresh)
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/db-execution-credentials", handleListDBExecCredentials(deps.DBExecCredentialService))
			r.Post("/admin/db-execution-credentials", handleCreateDBExecCredential(deps.DBExecCredentialService))
			r.Put("/admin/db-execution-credentials/{id}", handleUpdateDBExecCredential(deps.DBExecCredentialService))
			r.Delete("/admin/db-execution-credentials/{id}", handleDeleteDBExecCredential(deps.DBExecCredentialService))
			r.Post("/admin/db-execution-credentials/{id}/test", handleTestDBExecCredential(deps.DBExecCredentialService))
		})
	}

	if deps.DBDDLRunnerService != nil {
		router.Group(func(r chi.Router) {
			r.Use(fresh)
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/db-ddl-runners", handleListDBDDLRunners(deps.DBDDLRunnerService))
			r.Post("/admin/db-ddl-runners", handleCreateDBDDLRunner(deps.DBDDLRunnerService))
			r.Put("/admin/db-ddl-runners/{id}", handleUpdateDBDDLRunner(deps.DBDDLRunnerService))
			r.Post("/admin/db-ddl-runners/{id}/rotate-token", handleRotateDBDDLRunnerToken(deps.DBDDLRunnerService))
			r.Delete("/admin/db-ddl-runners/{id}", handleDeleteDBDDLRunner(deps.DBDDLRunnerService))
		})
	}

	if deps.SQLExecPlanService != nil {
		router.With(requireUser).Get("/changes/{id}/execution-plans", handleListChangeSQLExecutionPlans(deps.SQLExecPlanService))
		router.Group(func(r chi.Router) {
			r.Use(fresh)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/changes/{id}/execution-plans", handleCompileChangeSQLExecutionPlan(deps.SQLExecPlanService))
		})
	}

	if deps.SQLExecService != nil {
		router.With(requireUser).Get("/changes/{id}/execution", handleGetChangeSQLExecution(deps.SQLExecService))
		router.Group(func(r chi.Router) {
			r.Use(fresh)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/changes/{id}/execution", handleAdmitChangeSQLExecution(deps.SQLExecService))
			r.Post("/changes/{id}/execution/schedule", handleScheduleChangeSQLExecution(deps.SQLExecService))
			r.Post("/changes/{id}/execution/schedule/cancel", handleCancelChangeSQLExecutionSchedule(deps.SQLExecService))
			r.Post("/changes/{id}/execution/control", handleControlChangeSQLExecution(deps.SQLExecService))
			r.Post("/changes/{id}/execution/cut-over", handleApproveChangeSQLExecutionCutover(deps.SQLExecService))
			r.Post("/changes/{id}/execution/flashback-plan", handleRequestChangeSQLFlashbackPlan(deps.SQLExecService))
			r.Post("/changes/{id}/execution/rollback", handleRollbackChangeSQLExecution(deps.SQLExecService))
		})
		router.Group(func(r chi.Router) {
			r.Use(fresh)
			r.Use(requireAdminActor(emitter))
			r.Post("/changes/{id}/execution/reconcile", handleReconcileChangeSQLExecution(deps.SQLExecService))
		})
	}

	if deps.GitOpsSQLService != nil {
		router.Group(func(r chi.Router) {
			r.Use(fresh)
			r.Use(requireAdminActor(emitter))
			r.Get("/admin/gitops-sql-integrations", handleListGitOpsSQLIntegrations(deps.GitOpsSQLService))
			r.Post("/admin/gitops-sql-integrations", handleCreateGitOpsSQLIntegration(deps.GitOpsSQLService))
			r.Post("/admin/gitops-sql/rewrap", handleRewrapGitOpsSQLIntegrations(deps.GitOpsSQLService))
			r.Patch("/admin/gitops-sql-integrations/{id}", handleUpdateGitOpsSQLIntegration(deps.GitOpsSQLService))
			r.Post("/admin/gitops-sql-integrations/{id}/rotate-secret", handleRotateGitOpsSQLSecret(deps.GitOpsSQLService))
			r.Delete("/admin/gitops-sql-integrations/{id}", handleDeleteGitOpsSQLIntegration(deps.GitOpsSQLService))
		})
		router.With(requireUser).Get("/gitops-sql-revisions", handleListGitOpsSQLRevisions(deps.GitOpsSQLService))
		router.With(requireUser).Get("/gitops-sql-revisions/{id}", handleGetGitOpsSQLRevision(deps.GitOpsSQLService))
		router.Group(func(r chi.Router) {
			r.Use(fresh)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/gitops-sql-revisions/{id}/adopt", handleAdoptGitOpsSQLRevision(deps.GitOpsSQLService))
			r.Post("/gitops-sql-revisions/{id}/reject", handleRejectGitOpsSQLRevision(deps.GitOpsSQLService))
		})
	}

	if deps.SQLRolloutService != nil {
		router.With(requireUser).Get("/sql-rollout-pipelines", handleListSQLRolloutPipelines(deps.SQLRolloutService))
		router.With(requireUser).Get("/sql-rollout-pipelines/{id}", handleGetSQLRolloutPipeline(deps.SQLRolloutService))
		router.With(requireUser).Get("/sql-rollouts", handleListSQLRollouts(deps.SQLRolloutService))
		router.With(requireUser).Get("/sql-rollouts/{id}", handleGetSQLRollout(deps.SQLRolloutService))
		router.Group(func(r chi.Router) {
			r.Use(fresh)
			r.Use(requireNonViewerActor(emitter))
			r.Post("/sql-rollout-pipelines", handleCreateSQLRolloutPipeline(deps.SQLRolloutService))
			r.Put("/sql-rollout-pipelines/{id}", handleUpdateSQLRolloutPipeline(deps.SQLRolloutService))
			r.Delete("/sql-rollout-pipelines/{id}", handleDeleteSQLRolloutPipeline(deps.SQLRolloutService))
			r.Post("/sql-rollouts", handleCreateSQLRollout(deps.SQLRolloutService))
			r.Post("/sql-rollouts/{id}/stages/{stageOrdinal}/compile", handleCompileSQLRolloutStage(deps.SQLRolloutService))
			r.Post("/sql-rollouts/{id}/stages/{stageOrdinal}/submit", handleSubmitSQLRolloutStage(deps.SQLRolloutService))
			r.Post("/sql-rollouts/{id}/stages/{stageOrdinal}/approve", handleApproveSQLRolloutStage(deps.SQLRolloutService))
			r.Post("/sql-rollouts/{id}/stages/{stageOrdinal}/execute", handleExecuteSQLRolloutStage(deps.SQLRolloutService))
			r.Post("/sql-rollouts/{id}/pause", handlePauseSQLRollout(deps.SQLRolloutService))
			r.Post("/sql-rollouts/{id}/resume", handleResumeSQLRollout(deps.SQLRolloutService))
			r.Post("/sql-rollouts/{id}/cancel", handleCancelSQLRollout(deps.SQLRolloutService))
		})
	}

	if deps.ChangePreflightService != nil {
		router.With(fresh).Get("/sql-rollouts/{id}/stages/{stageOrdinal}/preflight", handleGetSQLRolloutStagePreflight(deps.ChangePreflightService))
	}
}
