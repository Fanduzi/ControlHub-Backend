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
}
